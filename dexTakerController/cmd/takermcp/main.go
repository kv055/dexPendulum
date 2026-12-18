// Command takermcp is a read-only MCP server (stdio) for diagnosing trades on
// the taker controller. It ships in the taker-controller image and talks to
// the controller's internal API over loopback:
//
//	ssh prod docker exec -i dexarbtrading-taker-controller-1 /taker-mcp
//
// See dexTakerController/docs/ops-mcp.md.
package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"dexTakerController/internal/opsmcp"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func main() {
	// stdout is the MCP channel; all logging must go to stderr.
	log.SetOutput(os.Stderr)
	log.SetPrefix("taker-mcp: ")

	baseURL := strings.TrimSpace(os.Getenv("TAKER_MCP_API_URL"))
	if baseURL == "" {
		baseURL = "http://127.0.0.1:5001"
	}
	secret := strings.TrimSpace(os.Getenv("INTERNAL_API_SECRET"))
	if secret == "" {
		log.Print("warning: INTERNAL_API_SECRET is empty; requests will be rejected unless the API runs with ALLOW_INSECURE_INTERNAL=true")
	}

	client, err := opsmcp.NewClient(baseURL, secret, nil)
	if err != nil {
		log.Fatal(err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	srv := opsmcp.NewServer(opsmcp.Config{Client: client})
	if err := srv.Run(ctx, &mcp.StdioTransport{}); err != nil && ctx.Err() == nil {
		log.Fatal(err)
	}
}
