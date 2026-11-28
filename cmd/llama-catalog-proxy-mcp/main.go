package main

import (
	"context"
	"fmt"
	"os"

	"github.com/JakeRoxs/llama-catalog-proxy/internal/agenttools"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func main() {
	os.Exit(run(context.Background()))
}

// run performs the MCP server startup sequence and returns the process exit
// code. main() owns os.Exit so that startup paths can be unit tested without
// terminating the test process. Environment validation and configuration
// errors exit 2; a runtime transport error exits 1.
func run(ctx context.Context) int {
	endpoint := os.Getenv("LLAMA_CATALOG_DIAGNOSTICS_URL")
	apiKey := os.Getenv("LLAMA_CATALOG_DIAGNOSTICS_API_KEY")
	if endpoint == "" || apiKey == "" {
		fmt.Fprintln(os.Stderr, "LLAMA_CATALOG_DIAGNOSTICS_URL and LLAMA_CATALOG_DIAGNOSTICS_API_KEY are required")
		return 2
	}

	server, err := agenttools.NewServer(endpoint, apiKey)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	if err := server.Run(ctx, &mcp.StdioTransport{}); err != nil {
		fmt.Fprintln(os.Stderr, "MCP server stopped:", err)
		return 1
	}
	return 0
}
