// Command controlhub-query-mcp exposes a user's governed query access over MCP stdio.
package main

import (
	"fmt"
	"os"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/fan/controlhub/internal/mcpserver"
)

func newUpstream(rawURL, token string, fixture bool) (*mcpserver.Upstream, error) {
	return mcpserver.NewUpstream(rawURL, token, fixture)
}

func newServer(up *mcpserver.Upstream) *mcp.Server {
	return mcpserver.NewQueryServer(up)
}

func run() error {
	return mcpserver.RunStdio(mcpserver.NewQueryServer)
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
