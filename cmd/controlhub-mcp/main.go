// Command controlhub-mcp exposes ControlHub inventory, topology, investigation,
// explain, and governed query tools over MCP stdio using a scoped personal token.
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
	return mcpserver.NewFullServer(up)
}

func run() error {
	return mcpserver.RunStdio(mcpserver.NewFullServer)
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
